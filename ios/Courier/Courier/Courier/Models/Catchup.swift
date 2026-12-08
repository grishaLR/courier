import Foundation

/// A stretch when Courier had nothing listening (GET /catchup), and what
/// catch-up found for this account from it.
struct CatchupWindow: Codable, Equatable, Identifiable {
    let from: String
    let to: String
    /// Catch-up has run for this account.
    let done: Bool
    /// Missed notifications it added to the inbox.
    let found: Int

    var id: String { from + "|" + to }

    var fromDate: Date? { Self.parse(from) }
    var toDate: Date? { Self.parse(to) }

    /// "Dec 7, 2:14 – 3:40 PM"
    var rangeText: String {
        guard let a = fromDate, let b = toDate else { return "" }
        let f = DateIntervalFormatter()
        f.dateStyle = .medium
        f.timeStyle = .short
        return f.string(from: a, to: b)
    }

    private static func parse(_ s: String) -> Date? {
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        if let d = f.date(from: s) { return d }
        f.formatOptions = [.withInternetDateTime]
        return f.date(from: s)
    }
}

struct CatchupResponse: Codable {
    let windows: [CatchupWindow]
    /// Catch-up is running for this account now (nil from older servers).
    var checking: Bool? = nil
}

enum CatchupDismissals {
    private static func key(_ did: String) -> String { "catchup.dismissed.\(did)" }

    static func dismissed(did: String) -> Set<String> {
        Set(UserDefaults.standard.stringArray(forKey: key(did)) ?? [])
    }

    /// Kept in the order dismissed, so the oldest go first past 50.
    static func dismiss(_ id: String, did: String) {
        var ids = UserDefaults.standard.stringArray(forKey: key(did)) ?? []
        ids.removeAll { $0 == id }
        ids.append(id)
        UserDefaults.standard.set(Array(ids.suffix(50)), forKey: key(did))
    }

    /// The window worth a banner: the latest one not dismissed that either
    /// hasn't been checked yet or found something.
    static func toShow(_ windows: [CatchupWindow], did: String) -> CatchupWindow? {
        let gone = dismissed(did: did)
        return windows.reversed().first { !gone.contains($0.id) && (!$0.done || $0.found > 0) }
    }
}

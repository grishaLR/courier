import Foundation
import Testing
@testable import Courier

struct CourierTests {

    private func notification(_ json: String) throws -> CourierNotification {
        try JSONDecoder().decode(CourierNotification.self, from: Data(json.utf8))
    }

    private let base = #""type":"like","fromDid":"did:plc:them","forDid":"did:plc:me","collection":"app.bsky.feed.like","uri":"at://did:plc:them/app.bsky.feed.like/1","createdAt":"2026-12-07T12:00:00Z""#

    @Test func decodesIncomplete() throws {
        let missing = try notification("{\(base),\"incomplete\":[\"profile\"]}")
        #expect(missing.isIncomplete)
        // Older servers don't send it.
        let complete = try notification("{\(base)}")
        #expect(!complete.isIncomplete)
    }

    /// Pull-to-refresh shows what the server filled in since.
    @Test func mergeTakesTheServersCopy() async throws {
        let stale = try notification("{\(base),\"incomplete\":[\"profile\"]}")
        let filled = try notification("{\(base),\"fromName\":\"Alice\"}")
        let merged = await NotificationCache.shared.merge(existing: [stale], incoming: [filled])
        #expect(merged.count == 1)
        #expect(merged.first?.fromName == "Alice")
        #expect(merged.first?.isIncomplete == false)
    }
}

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

    /// A comment's own words, and what it answered; older servers send neither.
    @Test func decodesContextText() throws {
        let reply = try notification("{\(base),\"subjectText\":\"theirs\",\"contextText\":\"yours\"}")
        #expect(reply.subjectText == "theirs")
        #expect(reply.contextText == "yours")
        #expect(try notification("{\(base)}").contextText == nil)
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

    @Test func catchupBannerShowsTheLatestWorthShowing() throws {
        let did = "did:plc:test-\(UUID().uuidString)"
        let unchecked = CatchupWindow(from: "2026-12-01T10:00:00Z", to: "2026-12-01T11:00:00Z", done: false, found: 0)
        let empty = CatchupWindow(from: "2026-12-03T10:00:00Z", to: "2026-12-03T11:00:00Z", done: true, found: 0)
        let found = CatchupWindow(from: "2026-12-05T10:00:00.123Z", to: "2026-12-05T11:00:00Z", done: true, found: 4)
        // Oldest first from the server; the latest worth showing wins, and
        // one that found nothing isn't shown.
        #expect(CatchupDismissals.toShow([unchecked, empty, found], did: did) == found)
        CatchupDismissals.dismiss(found.id, did: did)
        #expect(CatchupDismissals.toShow([unchecked, empty, found], did: did) == unchecked)
        #expect(found.fromDate != nil && !found.rangeText.isEmpty)
    }

    @Test func catchupDismissalsKeepTheLatest() {
        let did = "did:plc:test-\(UUID().uuidString)"
        for i in 0..<55 { CatchupDismissals.dismiss("w\(i)", did: did) }
        CatchupDismissals.dismiss("w10", did: did) // again: moves to the end
        let kept = CatchupDismissals.dismissed(did: did)
        #expect(kept.count == 50)
        #expect(kept.contains("w54") && kept.contains("w10"))
        #expect(!kept.contains("w0") && !kept.contains("w4") && kept.contains("w5"))
    }

    @Test func catchupResponseDecodesChecking() throws {
        let now = try JSONDecoder().decode(CatchupResponse.self, from: Data(#"{"windows":[],"checking":true}"#.utf8))
        #expect(now.checking == true)
        let older = try JSONDecoder().decode(CatchupResponse.self, from: Data(#"{"windows":[]}"#.utf8))
        #expect(older.checking == nil)
    }

    @Test func decodesHydrateBatch() throws {
        let json = "{\"notifications\":[{\(base)}],\"notReached\":[\"at://later\"]}"
        let batch = try JSONDecoder().decode(HydrateBatch.self, from: Data(json.utf8))
        #expect(batch.notifications.count == 1)
        #expect(batch.notReached == ["at://later"])
        // All reached: the list is left out.
        let all = try JSONDecoder().decode(HydrateBatch.self, from: Data(#"{"notifications":[]}"#.utf8))
        #expect(all.notReached == nil)
    }
}

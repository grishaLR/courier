import Foundation
import Testing
@testable import Courier

struct CourierTests {

    private func notification(_ json: String) throws -> CourierNotification {
        try JSONDecoder().decode(CourierNotification.self, from: Data(json.utf8))
    }

    private let base = #""type":"like","fromDid":"did:plc:them","forDid":"did:plc:me","collection":"app.bsky.feed.like","uri":"at://did:plc:them/app.bsky.feed.like/1","createdAt":"2026-12-07T12:00:00Z""#

    private let threadBase = #""type":"thread","fromDid":"did:plc:carol","forDid":"did:plc:me","collection":"app.bsky.feed.post","uri":"at://did:plc:carol/app.bsky.feed.post/r","subjectUri":"at://did:plc:bob/app.bsky.feed.post/p","threadRoot":"at://did:plc:me/app.bsky.feed.post/root","createdAt":"2026-12-08T12:00:00Z""#

    /// A reply in a followed thread, alone or standing for a burst.
    @Test func decodesThreadRows() throws {
        let one = try notification("{\(threadBase)}")
        #expect(one.type == .thread)
        #expect(one.threadRoot == "at://did:plc:me/app.bsky.feed.post/root")
        #expect(one.actionText == "replied in a thread you follow")
        #expect(try notification("{\(threadBase),\"count\":4}").actionText == "and 3 others replied in a thread you follow")
        #expect(try notification("{\(threadBase),\"count\":2}").actionText == "and 1 other replied in a thread you follow")
    }

    @Test func decodesThreadList() throws {
        let json = #"{"threads":[{"root":"at://did:plc:me/app.bsky.feed.post/root","anchors":["at://did:plc:me/app.bsky.feed.post/root"],"how":"manual","title":"hello","followedAt":"2026-12-08T10:00:00Z","lastActivity":"2026-12-08T11:00:00Z"},{"root":"at://x/app.bsky.feed.post/y","anchors":[],"how":"replied","followedAt":"2026-12-08T10:00:00Z","lastActivity":"2026-12-08T10:00:00.5Z"}],"max":50}"#
        let list = try JSONDecoder().decode(ThreadList.self, from: Data(json.utf8))
        #expect(list.max == 50)
        #expect(list.threads.count == 2)
        #expect(list.threads[0].title == "hello")
        #expect(list.threads[1].title == nil)
        #expect(list.threads[0].lastActivityDate != nil)
        #expect(list.threads[1].lastActivityDate != nil)
    }

    /// Which post a row follows from: yours for a reply, theirs otherwise;
    /// nothing outside Bluesky posts.
    @Test @MainActor func threadAnchors() throws {
        let reply = try notification(#"{"type":"reply","fromDid":"did:plc:bob","forDid":"did:plc:me","collection":"app.bsky.feed.post","uri":"at://did:plc:bob/app.bsky.feed.post/b","subjectUri":"at://did:plc:me/app.bsky.feed.post/mine","createdAt":"2026-12-08T12:00:00Z"}"#)
        #expect(ThreadFollows.anchor(for: reply) == "at://did:plc:me/app.bsky.feed.post/mine")
        #expect(ThreadFollows.anchor(for: try notification("{\(threadBase)}")) == "at://did:plc:carol/app.bsky.feed.post/r")
        #expect(ThreadFollows.anchor(for: try notification("{\(base)}")) == nil)
    }

    /// The account's devices, as GET /devices sends them.
    @Test func decodesDevices() throws {
        let json = #"{"devices":[{"id":"phone","name":"iPhone","platform":"ios","canPush":true,"addedAt":1765300000,"lastSeen":1765390000,"current":true},{"id":"t-1a2b","platform":"android","canPush":false,"addedAt":1765300000,"lastSeen":1765300000,"current":false}],"max":10}"#
        let list = try JSONDecoder().decode(DeviceList.self, from: Data(json.utf8))
        #expect(list.max == 10)
        #expect(list.devices.count == 2)
        #expect(list.devices[0].current && list.devices[0].displayName == "iPhone")
        #expect(list.devices[1].displayName == "Android")
        #expect(!list.devices[1].canPush)
        #expect(list.devices[0].lastSeenDate == Date(timeIntervalSince1970: 1765390000))
    }

    /// The install ID is made once and kept.
    @Test func installIDIsStable() throws {
        let id = try #require(DeviceIdentity.id)
        #expect(DeviceIdentity.id == id)
        #expect(UUID(uuidString: id) != nil)
    }

    /// An Android device gets a phone icon, not an iPhone.
    @Test func deviceSymbolFollowsPlatform() {
        let android = DeviceInfo(id: "a", name: "Google Pixel 8", platform: "android", canPush: true, addedAt: 0, lastSeen: 0, current: false)
        let ipad = DeviceInfo(id: "b", name: "iPad", platform: "ios", canPush: true, addedAt: 0, lastSeen: 0, current: false)
        #expect(android.symbol == "candybarphone")
        #expect(ipad.symbol == "ipad")
    }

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

    @Test func decodesDetails() throws {
        let json = #"{"theirs":{"uri":"at://did:plc:them/app.bsky.feed.post/r","text":"look","media":[{"kind":"image","thumb":"t","full":"f","alt":"a cat","aspectRatio":{"width":3,"height":4}},{"kind":"video"}],"mediaCount":6},"subject":{"uri":"at://did:plc:me/app.bsky.feed.post/p","missing":true}}"#
        let d = try JSONDecoder().decode(NotificationDetails.self, from: Data(json.utf8))
        #expect(d.theirs?.text == "look")
        #expect(d.theirs?.items.count == 2)
        #expect(d.theirs?.more == 4)
        #expect(d.theirs?.items.first?.aspectRatio?.value == 0.75)
        #expect(d.theirs?.items.last?.isVideo == true)
        #expect(d.subject?.missing == true)
        #expect(d.theirs?.sensitive == nil)
        let hidden = try JSONDecoder().decode(DetailSide.self, from: Data(#"{"uri":"at://x/y/z","sensitive":true}"#.utf8))
        #expect(hidden.sensitive == true)
        #expect(d.subject?.items.isEmpty == true)
        #expect(d.subject?.more == 0)
        // Nothing worth showing: both sides left out.
        #expect(try JSONDecoder().decode(NotificationDetails.self, from: Data("{}".utf8)).isEmpty)
    }

    /// Open rows are kept by id; a refresh hands back new copies (here with
    /// a refilled preview), which must keep the same id to stay open.
    @Test func expandedRowSurvivesRefresh() throws {
        let before = try notification("{\(base)}")
        let after = try notification("{\(base),\"subjectText\":\"filled in\"}")
        let expanded: Set<String> = [before.id]
        #expect(expanded.contains(after.id))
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

    // A follow's details are who followed; the bio shows, the handle
    // stands in for a missing name.
    @Test func decodesProfileCard() throws {
        let json = #"{"profile":{"did":"did:plc:them","handle":"them.test","description":"I make things","sensitive":true}}"#
        let d = try JSONDecoder().decode(NotificationDetails.self, from: Data(json.utf8))
        #expect(!d.isEmpty)
        #expect(d.profile?.name == "them.test")
        #expect(d.profile?.description == "I make things")
        #expect(d.profile?.sensitive == true)
        #expect(try JSONDecoder().decode(NotificationDetails.self, from: Data("{}".utf8)).isEmpty)
    }

    // Your Devices shows the latest sign of use: registering, or using a
    // notification.
    @Test func deviceLastActive() throws {
        let registered = #"{"id":"a","platform":"ios","canPush":true,"addedAt":1,"lastSeen":100,"current":false}"#
        var d = try JSONDecoder().decode(DeviceInfo.self, from: Data(registered.utf8))
        #expect(d.lastSeenDate.timeIntervalSince1970 == 100)
        d.activeAt = 500
        #expect(d.lastSeenDate.timeIntervalSince1970 == 500)
        d.activeAt = 50
        #expect(d.lastSeenDate.timeIntervalSince1970 == 100)
    }

    // Details that only failed to load show nothing: the expanded view
    // keeps the push's own text.
    @Test func detailsWithNothingToShow() throws {
        let missing = try JSONDecoder().decode(NotificationDetails.self, from: Data(#"{"theirs":{"uri":"at://x","missing":true}}"#.utf8))
        #expect(!missing.isEmpty)
        #expect(!missing.hasContent)
        let text = try JSONDecoder().decode(NotificationDetails.self, from: Data(#"{"subject":{"uri":"at://x","text":"hi"}}"#.utf8))
        #expect(text.hasContent)
    }
}

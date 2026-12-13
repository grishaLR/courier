import Foundation
import Testing
@testable import Courier

struct InboxGroupTests {
    private let post = "at://did:plc:me/app.bsky.feed.post/p"

    private func notif(_ type: String, from: String, at time: String, subject: String? = nil,
                       collection: String = "app.bsky.feed.like", extra: String = "") throws -> CourierNotification {
        var fields = [
            #""type":"\#(type)""#, #""fromDid":"\#(from)""#, #""forDid":"did:plc:me""#,
            #""collection":"\#(collection)""#, #""uri":"at://\#(from)/\#(collection)/\#(time)""#,
            #""fromName":"\#(from.replacingOccurrences(of: "did:plc:", with: ""))""#,
            #""createdAt":"2026-12-13T\#(time)Z""#,
        ]
        if let subject { fields.append(#""subjectUri":"\#(subject)""#) }
        if !extra.isEmpty { fields.append(extra) }
        return try JSONDecoder().decode(CourierNotification.self, from: Data("{\(fields.joined(separator: ","))}".utf8))
    }

    @Test func groupsLikesAndRepostsOnOnePost() throws {
        let list = [
            try notif("like", from: "did:plc:alice", at: "12:10:00", subject: post),
            try notif("reply", from: "did:plc:dan", at: "12:09:00", subject: post, collection: "app.bsky.feed.post"),
            try notif("repost", from: "did:plc:bob", at: "12:08:00", subject: post, collection: "app.bsky.feed.repost"),
            try notif("like", from: "did:plc:carol", at: "12:05:00", subject: post),
            try notif("like", from: "did:plc:erin", at: "12:01:00", subject: post),
        ]
        let rows = InboxGrouping.group(list)
        #expect(rows.count == 2)
        #expect(rows[0].members.count == 4)
        #expect(rows[0].who == "alice and 2 others")
        #expect(rows[0].action == "liked your post · 1 repost")
        #expect(rows[1].newest.type == .reply) // a reply stands alone, after the group's newest
    }

    @Test func endsAGroupAfterThirtyQuietMinutes() throws {
        let rows = InboxGrouping.group([
            try notif("like", from: "did:plc:alice", at: "13:00:00", subject: post),
            try notif("like", from: "did:plc:bob", at: "12:40:00", subject: post),
            try notif("like", from: "did:plc:carol", at: "12:05:00", subject: post), // 35 min before bob's
        ])
        #expect(rows.map(\.members.count) == [2, 1])
    }

    @Test func keepsPostsAppsAndOddOnesApart() throws {
        let rows = InboxGrouping.group([
            try notif("like", from: "did:plc:alice", at: "12:03:00", subject: post),
            try notif("like", from: "did:plc:bob", at: "12:02:00", subject: post + "2"),
            try notif("follow", from: "did:plc:carol", at: "12:01:30", collection: "app.bsky.graph.follow"),
            try notif("follow", from: "did:plc:dan", at: "12:01:00", collection: "sh.tangled.graph.follow"),
            try notif("like", from: "did:plc:erin", at: "12:00:30", subject: post, extra: #""incomplete":["profile"]"#),
            try notif("like", from: "did:plc:fay", at: "12:00:10", subject: post,
                      extra: #""threadRoot":"at://did:plc:me/app.bsky.feed.post/root""#),
        ])
        #expect(rows.allSatisfy { !$0.isGroup })
    }

    @Test func groupsFollowsPerApp() throws {
        let rows = InboxGrouping.group([
            try notif("follow", from: "did:plc:alice", at: "12:02:00", collection: "app.bsky.graph.follow"),
            try notif("follow", from: "did:plc:bob", at: "12:01:00", collection: "app.bsky.graph.follow"),
        ])
        #expect(rows.count == 1)
        #expect(rows[0].who == "alice and 1 other")
        #expect(rows[0].action == "followed you")
    }

    @Test func countsEachPersonOnce() throws {
        let rows = InboxGrouping.group([
            try notif("like", from: "did:plc:alice", at: "12:02:00", subject: post),
            try notif("like", from: "did:plc:alice", at: "12:01:00", subject: post),
        ])
        #expect(rows[0].who == "alice")
        #expect(rows[0].lines.count == 1)
    }

    @Test func keepsItsIdAsItGrows() throws {
        let older = try notif("like", from: "did:plc:bob", at: "12:01:00", subject: post)
        let a = InboxGrouping.group([try notif("like", from: "did:plc:alice", at: "12:02:00", subject: post), older])
        let b = InboxGrouping.group([try notif("like", from: "did:plc:carol", at: "12:03:00", subject: post)] + a[0].members)
        #expect(a[0].id == b[0].id)
    }
}

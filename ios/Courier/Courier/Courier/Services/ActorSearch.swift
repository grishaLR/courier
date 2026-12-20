import Foundation

/// An account as the typeahead and Bluesky's profiles give it.
struct ActorResult: Codable, Identifiable {
    let did: String
    let handle: String
    let displayName: String?
    let avatar: String?

    var id: String { did }
}

/// Finds accounts: by what's typed (sign-in, live streams), or by DID.
enum ActorSearch {
    /// A typed handle as a match's would read: no leading "@".
    static func handle(from query: String) -> String {
        query.hasPrefix("@") ? String(query.dropFirst()) : query
    }

    /// Accounts matching what's typed so far.
    static func typeahead(_ query: String) async throws -> [ActorResult] {
        struct Response: Decodable { let actors: [ActorResult] }
        let encoded = query.addingPercentEncoding(withAllowedCharacters: .urlQueryAllowed) ?? query
        guard let url = URL(string: "https://typeahead.waow.tech/xrpc/app.bsky.actor.searchActorsTypeahead?q=\(encoded)&limit=6") else { return [] }
        var req = URLRequest(url: url)
        req.addValue("courier.social", forHTTPHeaderField: "X-Client")
        let (data, _) = try await URLSession.shared.data(for: req)
        return try JSONDecoder().decode(Response.self, from: data).actors
    }

    /// The accounts' public profiles, by DID. Ones that can't be read are
    /// left out.
    static func profiles(dids: [String]) async -> [String: ActorResult] {
        struct Response: Decodable { let profiles: [ActorResult] }
        var found: [String: ActorResult] = [:]
        // getProfiles takes 25 at a time.
        for start in stride(from: 0, to: dids.count, by: 25) {
            var components = URLComponents(string: "https://public.api.bsky.app/xrpc/app.bsky.actor.getProfiles")!
            components.queryItems = dids[start..<min(start + 25, dids.count)].map { URLQueryItem(name: "actors", value: $0) }
            guard let url = components.url else { continue }
            var request = URLRequest(url: url)
            request.timeoutInterval = 10
            guard let (data, _) = try? await URLSession.shared.data(for: request),
                  let response = try? JSONDecoder().decode(Response.self, from: data) else { continue }
            for profile in response.profiles { found[profile.did] = profile }
        }
        return found
    }
}

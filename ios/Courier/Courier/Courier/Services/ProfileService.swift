import Foundation

/// Reads an account's public Bluesky profile: its handle and avatar.
enum ProfileService {
    struct Profile: Decodable {
        let handle: String?
        let avatar: String?
    }

    /// Returns nil on any failure; callers keep what they had.
    static func fetch(did: String) async -> Profile? {
        var components = URLComponents(string: "https://public.api.bsky.app/xrpc/app.bsky.actor.getProfile")!
        components.queryItems = [URLQueryItem(name: "actor", value: did)]
        guard let url = components.url else { return nil }
        var request = URLRequest(url: url)
        request.timeoutInterval = 10
        guard let (data, response) = try? await URLSession.shared.data(for: request),
              (response as? HTTPURLResponse)?.statusCode == 200 else { return nil }
        return try? JSONDecoder().decode(Profile.self, from: data)
    }
}

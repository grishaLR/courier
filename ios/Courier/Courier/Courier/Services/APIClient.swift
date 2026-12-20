import Foundation
import UserNotifications

actor APIClient {
    static let shared = APIClient()

    let baseURLValue: URL
    private let session: URLSession

    private var baseURL: URL { baseURLValue }

    private init() {
        #if DEBUG
        self.baseURLValue = URL(string: "http://localhost:8080")!
        #else
        self.baseURLValue = URL(string: "https://api.courier.social")!
        #endif
        self.session = URLSession.shared
    }

    // MARK: - Auth

    struct ChallengeResponse: Codable {
        let challenge: String
    }

    struct VerifyResponse: Codable {
        let did: String
        let verified: Bool
    }

    func requestChallenge(did: String) async throws -> String {
        let body = ["did": did]
        let resp: ChallengeResponse = try await post("/auth/challenge", body: body)
        return resp.challenge
    }

    func verifyChallenge(did: String, signature: Data) async throws -> VerifyResponse {
        let body: [String: String] = [
            "did": did,
            "signature": signature.base64EncodedString(),
            "encoding": "base64"
        ]
        return try await post("/auth/verify", body: body)
    }

    // MARK: - Registration

    struct RegisterResponse: Codable {
        let did: String
        let status: String
    }

    /// Registers the device for an account. `sessionToken` names the account's
    /// session when it isn't the active one (adding an account).
    func register(handle: String?, did: String?, deviceToken: String, platform: String = "ios", preferences: Preferences? = nil, sessionToken: String? = nil) async throws -> RegisterResponse {
        var body: [String: Any] = [
            "deviceToken": deviceToken,
            "platform": platform,
            "deviceName": DeviceIdentity.name,
        ]
        if let on = await Self.notificationsOn() { body["notificationsOn"] = on }
        if let handle { body["handle"] = handle }
        if let did { body["did"] = did }
        if let preferences {
            let data = try JSONEncoder().encode(preferences)
            body["preferences"] = try JSONSerialization.jsonObject(with: data)
        }
        return try await post("/register", body: body, sessionToken: sessionToken)
    }

    func updatePreferences(did: String, preferences: Preferences) async throws {
        var req = try makeRequest("/preferences", method: "PUT")
        req.addValue(did, forHTTPHeaderField: "X-DID")
        req.httpBody = try JSONEncoder().encode(preferences)
        let (_, response) = try await session.data(for: req)
        try checkResponse(response)
    }

    /// Updates the device token for the account whose session is `sessionToken`
    /// (default: the active one).
    /// `notificationsOn` is sent as given (read once by the caller, so what
    /// it saves as reported is what was sent).
    func updateDeviceToken(token: String, sessionToken: String? = nil, notificationsOn: Bool?) async throws {
        var req = try makeRequest("/device-token", method: "PUT", sessionToken: sessionToken)
        // Name the platform: without it the server keeps the account's
        // stored one, which is Android if the account last registered there.
        var body: [String: Any] = ["deviceToken": token, "platform": "ios", "deviceName": DeviceIdentity.name]
        // With it, the server signs out a device whose notifications have
        // been off for two weeks (and stops when they're back on).
        if let notificationsOn { body["notificationsOn"] = notificationsOn }
        req.httpBody = try JSONSerialization.data(withJSONObject: body)
        let (_, response) = try await session.data(for: req)
        try checkResponse(response)
    }

    /// Tells the server whether this device lets Courier show
    /// notifications, token or not.
    func setNotifications(on: Bool, sessionToken: String) async throws {
        var req = try makeRequest("/devices/current", method: "PUT", sessionToken: sessionToken)
        req.httpBody = try JSONSerialization.data(withJSONObject: ["notificationsOn": on])
        let (_, response) = try await session.data(for: req)
        try checkResponse(response)
    }

    /// Someone used one of this device's notifications (tapped an action):
    /// shown as the device's last activity in Your Devices.
    func markActive(sessionToken: String) async throws {
        let req = try makeRequest("/devices/current/active", method: "POST", sessionToken: sessionToken)
        let (_, response) = try await session.data(for: req)
        try checkResponse(response)
    }

    /// Approves the stale sweep's report named by sig (admins only).
    /// Returns what was done. 409: the report changed, a new one is on
    /// its way.
    func approveSweep(sig: String, sessionToken: String) async throws -> String {
        var req = try makeRequest("/admin/sweep/apply", method: "POST", sessionToken: sessionToken)
        req.httpBody = try JSONSerialization.data(withJSONObject: ["sig": sig])
        let (data, response) = try await session.data(for: req)
        try checkResponse(response)
        struct Done: Decodable { let summary: String }
        return try JSONDecoder().decode(Done.self, from: data).summary
    }

    func unregister(did: String) async throws {
        var req = try makeRequest("/unregister", method: "DELETE")
        req.addValue(did, forHTTPHeaderField: "X-DID")
        let (_, response) = try await session.data(for: req)
        try checkResponse(response)
    }

    /// Sends a concern from "Report a concern" (POST /report). 429: too
    /// many reports in the last hour.
    func sendReport(category: String, subject: String, text: String) async throws {
        var req = try makeRequest("/report", method: "POST")
        req.httpBody = try JSONSerialization.data(withJSONObject: ["category": category, "subject": subject, "text": text])
        let (_, response) = try await session.data(for: req)
        try checkResponse(response)
    }

    /// Deletes everything Courier keeps for the account, from every device,
    /// and ends all of its sign-ins (DELETE /account).
    func deleteAccount(did: String) async throws {
        var req = try makeRequest("/account", method: "DELETE")
        req.addValue(did, forHTTPHeaderField: "X-DID")
        let (_, response) = try await session.data(for: req)
        try checkResponse(response)
    }

    /// Stops pushes to a device token without a session: the sign-out
    /// fallback for when DELETE /unregister fails. With `did`, only that
    /// account's pushes stop; the phone's other accounts keep theirs.
    func releaseDeviceToken(_ token: String, did: String? = nil) async throws {
        var req = try makeRequest("/device-token/release", method: "POST")
        var body = ["deviceToken": token]
        if let did { body["did"] = did }
        req.httpBody = try JSONSerialization.data(withJSONObject: body)
        let (_, response) = try await session.data(for: req)
        try checkResponse(response)
    }

    // MARK: - Notifications

    func getNotifications(did: String) async throws -> [CourierNotification] {
        return try await get("/notifications/\(did)")
    }

    func clearNotifications() async throws {
        let req = try makeRequest("/notifications", method: "DELETE")
        let (_, response) = try await session.data(for: req)
        try checkResponse(response)
    }

    func deleteNotification(uri: String) async throws {
        var req = try makeRequest("/notifications/delete", method: "POST")
        req.httpBody = try JSONSerialization.data(withJSONObject: ["uri": uri])
        let (_, response) = try await session.data(for: req)
        try checkResponse(response)
    }

    /// Fills in details a service failed to give; returns the notification.
    func hydrateNotification(uri: String) async throws -> CourierNotification {
        var req = try makeRequest("/notifications/hydrate", method: "POST")
        req.httpBody = try JSONSerialization.data(withJSONObject: ["uri": uri])
        let (data, response) = try await session.data(for: req)
        try checkResponse(response)
        return try JSONDecoder().decode(CourierNotification.self, from: data)
    }

    /// "See more": the full text and media of a notification's records.
    func notificationDetails(uri: String) async throws -> NotificationDetails {
        var req = try makeRequest("/notifications/details", method: "POST")
        req.httpBody = try JSONSerialization.data(withJSONObject: ["uri": uri])
        let (data, response) = try await session.data(for: req)
        try checkResponse(response)
        return try JSONDecoder().decode(NotificationDetails.self, from: data)
    }

    /// "Load all details": fills in many at once (up to 30), in one
    /// request. Rows the server no longer has are left out; `notReached`
    /// are the ones it ran out of time for (untried).
    func hydrateNotifications(uris: [String]) async throws -> HydrateBatch {
        var req = try makeRequest("/notifications/hydrate", method: "POST")
        req.httpBody = try JSONSerialization.data(withJSONObject: ["uris": uris])
        let (data, response) = try await session.data(for: req)
        try checkResponse(response)
        return try JSONDecoder().decode(HydrateBatch.self, from: data)
    }

    // MARK: - Threads

    /// Follows the thread uri is in, from uri: replies under it notify.
    func followThread(uri: String) async throws -> ThreadFollow {
        var req = try makeRequest("/threads/follow", method: "POST")
        req.httpBody = try JSONSerialization.data(withJSONObject: ["uri": uri])
        let (data, response) = try await session.data(for: req)
        try checkResponse(response)
        return try JSONDecoder().decode(ThreadFollow.self, from: data)
    }

    /// Stops following the thread uri is in; returns its root.
    func silenceThread(uri: String, sessionToken: String? = nil) async throws -> String {
        var req = try makeRequest("/threads/silence", method: "POST", sessionToken: sessionToken)
        req.httpBody = try JSONSerialization.data(withJSONObject: ["uri": uri])
        let (data, response) = try await session.data(for: req)
        try checkResponse(response)
        struct Silenced: Decodable { let root: String }
        return try JSONDecoder().decode(Silenced.self, from: data).root
    }

    func listThreads() async throws -> ThreadList {
        return try await get("/threads")
    }

    // MARK: - Missed activity

    /// Recent stretches Courier wasn't listening, and what catch-up found.
    func getCatchup() async throws -> CatchupResponse {
        return try await get("/catchup")
    }

    /// Runs catch-up for this account now; returns the same as getCatchup.
    func runCatchup() async throws -> CatchupResponse {
        let req = try makeRequest("/catchup", method: "POST")
        let (data, response) = try await session.data(for: req)
        try checkResponse(response)
        return try JSONDecoder().decode(CatchupResponse.self, from: data)
    }

    // MARK: - Status

    func getStatus() async throws -> ServiceStatus {
        let req = try makeRequest("/status", method: "GET")
        let (data, response) = try await session.data(for: req)
        try checkResponse(response)
        return try ServiceStatus.decoder.decode(ServiceStatus.self, from: data)
    }

    /// Sends a test push to this device, or with `deviceID` to another of
    /// the account's devices. The server explains a failure in the body, so
    /// it's read whatever the status code.
    func sendTestPush(deviceID: String? = nil) async throws -> TestPushResult {
        let path = deviceID.map { "/devices/\($0)/test" } ?? "/notifications/test"
        let req = try makeRequest(path, method: "POST")
        let (data, response) = try await session.data(for: req)
        if let result = try? ServiceStatus.decoder.decode(TestPushResult.self, from: data) {
            return result
        }
        try checkResponse(response)
        throw APIError.invalidResponse
    }

    // MARK: - Devices

    /// Whether this device lets Courier show notifications; nil before
    /// it's been asked.
    static func notificationsOn() async -> Bool? {
        switch await UNUserNotificationCenter.current().notificationSettings().authorizationStatus {
        case .authorized, .provisional, .ephemeral: return true
        case .denied: return false
        default: return nil
        }
    }

    /// Where this account's pushes go.
    func listDevices() async throws -> DeviceList {
        return try await get("/devices")
    }

    /// Stops pushes to another of the account's devices and signs it out.
    func removeDevice(id: String) async throws {
        let req = try makeRequest("/devices/\(id)", method: "DELETE")
        let (_, response) = try await session.data(for: req)
        try checkResponse(response)
    }

    // MARK: - App Registry

    struct SuggestResponse: Codable {
        let status: String
    }

    func suggestApp(collection: String, appName: String, appURL: String) async throws {
        let body: [String: String] = [
            "collection": collection,
            "appName": appName,
            "appURL": appURL
        ]
        let _: SuggestResponse = try await post("/apps/suggest", body: body)
    }

    // MARK: - Bluesky Preferences

    /// Saves one kind of Bluesky notification's setting ("all", "follows"
    /// or "off"); the server keeps the others.
    func setBlueskyPreference(_ kind: String, to level: String) async throws {
        var req = try makeRequest("/preferences/bluesky", method: "PUT")
        req.httpBody = try JSONEncoder().encode([kind: level])
        let (_, response) = try await session.data(for: req)
        try checkResponse(response)
    }

    // MARK: - Live Streams

    /// Whose streams on Stream.place notify you.
    /// `sessionToken`: the account's (default: the active one).
    func getLiveSettings(sessionToken: String? = nil) async throws -> LiveSettings {
        let req = try makeRequest("/preferences/live", method: "GET", sessionToken: sessionToken)
        let (data, response) = try await session.data(for: req)
        try checkResponse(response)
        return try JSONDecoder().decode(LiveSettings.self, from: data)
    }

    func setLiveLevel(_ level: String, sessionToken: String? = nil) async throws {
        var req = try makeRequest("/preferences/live", method: "PUT", sessionToken: sessionToken)
        req.httpBody = try JSONEncoder().encode(["level": level])
        let (_, response) = try await session.data(for: req)
        try checkResponse(response)
    }

    /// Adds someone by DID or full handle. 404: no such account; 409: the
    /// list is full.
    func addLivePerson(_ actor: String) async throws -> LiveSettings.Person {
        var req = try makeRequest("/preferences/live/people", method: "POST")
        req.httpBody = try JSONEncoder().encode(["actor": actor])
        let (data, response) = try await session.data(for: req)
        try checkResponse(response)
        return try JSONDecoder().decode(LiveSettings.Person.self, from: data)
    }

    func removeLivePerson(_ did: String) async throws {
        let req = try makeRequest("/preferences/live/people?did=\(did)", method: "DELETE")
        let (_, response) = try await session.data(for: req)
        try checkResponse(response)
    }

    // MARK: - Per-app Preferences

    /// Turns one app's notifications on or off; the server keeps the
    /// others (it merges what's sent into what's saved).
    func setAppEnabled(_ collectionPrefix: String, enabled: Bool) async throws {
        var req = try makeRequest("/catalog/user/prefs", method: "PUT")
        req.httpBody = try JSONEncoder().encode([collectionPrefix: enabled])
        let (_, response) = try await session.data(for: req)
        try checkResponse(response)
    }

    // MARK: - Preferred Apps

    func getAlternatives(prefix: String) async throws -> [AppInfo] {
        return try await get("/catalog/alternatives?prefix=\(prefix)")
    }

    func getPreferredApps(did: String) async throws -> [String: String] {
        return try await get("/catalog/user/preferred?did=\(did)")
    }

    func setPreferredApps(did: String, prefs: [String: String]) async throws {
        var req = try makeRequest("/catalog/user/preferred", method: "PUT")
        req.addValue(did, forHTTPHeaderField: "X-DID")
        req.httpBody = try JSONSerialization.data(withJSONObject: prefs)
        let (_, response) = try await session.data(for: req)
        try checkResponse(response)
    }

    // MARK: - Blog Subscriptions

    struct BlogSub: Codable, Identifiable {
        let publicationUri: String
        let authorDid: String
        let blogName: String
        let platform: String
        let webUrl: String?
        let iconUrl: String?
        var enabled: Bool

        var id: String { publicationUri }
    }

    func getBlogSubs() async throws -> [BlogSub] {
        return try await get("/subscriptions/blogs")
    }

    func setBlogPref(publicationUri: String, enabled: Bool) async throws {
        var req = try makeRequest("/subscriptions/blogs", method: "PUT")
        req.httpBody = try JSONSerialization.data(withJSONObject: [
            "publicationUri": publicationUri,
            "enabled": enabled
        ])
        let (_, response) = try await session.data(for: req)
        try checkResponse(response)
    }

    func refreshBlogSubs() async throws -> [BlogSub] {
        var req = try makeRequest("/subscriptions/blogs/refresh", method: "POST")
        req.httpBody = Data("{}".utf8)
        let (data, response) = try await session.data(for: req)
        try checkResponse(response)
        return try JSONDecoder().decode([BlogSub].self, from: data)
    }

    // MARK: - Connected apps

    /// An app that delivers notifications by pushing to Courier (e.g. Colibri),
    /// because its data is private and not visible on the network.
    struct ConnectableApp: Codable, Identifiable {
        let app: String
        let appName: String
        let appUrl: String
        let faviconUrl: String?
        var connected: Bool

        var id: String { app }
    }

    func listConnections() async throws -> [ConnectableApp] {
        return try await get("/connect")
    }

    /// Starts the "connect" sign-in; returns the permission prompt URL.
    func startConnect(app: String) async throws -> String {
        struct StartResponse: Decodable { let authorizationURL: String }
        let resp: StartResponse = try await post("/connect/\(app)/start", body: ["mobile": true])
        return resp.authorizationURL
    }

    func disconnect(app: String) async throws {
        let req = try makeRequest("/connect/\(app)", method: "DELETE")
        let (_, response) = try await session.data(for: req)
        try checkResponse(response)
    }

    // MARK: - Networking

    func get<T: Decodable>(_ path: String) async throws -> T {
        let req = try makeRequest(path, method: "GET")
        let (data, response) = try await session.data(for: req)
        try checkResponse(response)
        return try JSONDecoder().decode(T.self, from: data)
    }

    private func post<T: Decodable>(_ path: String, body: Any, sessionToken: String? = nil) async throws -> T {
        var req = try makeRequest(path, method: "POST", sessionToken: sessionToken)
        req.httpBody = try JSONSerialization.data(withJSONObject: body)
        let (data, response) = try await session.data(for: req)
        try checkResponse(response)
        return try JSONDecoder().decode(T.self, from: data)
    }

    private var _sessionToken: String?

    func setSessionToken(_ token: String?) {
        _sessionToken = token
    }

    func makeRequest(_ path: String, method: String, sessionToken: String? = nil) throws -> URLRequest {
        guard let url = URL(string: path, relativeTo: baseURL) else {
            throw APIError.invalidURL
        }
        var req = URLRequest(url: url)
        req.httpMethod = method
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        if let token = sessionToken ?? _sessionToken {
            req.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        }
        // Which of the account's devices this is.
        if let id = DeviceIdentity.id {
            req.setValue(id, forHTTPHeaderField: "X-Courier-Device")
        }
        return req
    }

    private func checkResponse(_ response: URLResponse) throws {
        guard let http = response as? HTTPURLResponse else {
            throw APIError.invalidResponse
        }
        guard (200...299).contains(http.statusCode) else {
            throw APIError.httpError(http.statusCode)
        }
    }
}

struct HydrateBatch: Decodable {
    let notifications: [CourierNotification]
    var notReached: [String]? = nil
}

enum APIError: LocalizedError {
    case invalidURL
    case invalidResponse
    case httpError(Int)

    var errorDescription: String? {
        switch self {
        case .invalidURL: return "Invalid URL"
        case .invalidResponse: return "Invalid response"
        case .httpError(let code): return "HTTP error \(code)"
        }
    }
}

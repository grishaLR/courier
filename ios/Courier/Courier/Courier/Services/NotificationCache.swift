import Foundation

/// Caches notifications locally on device using UserDefaults.
/// One cache per account, cleared when that account signs out.
actor NotificationCache {
    static let shared = NotificationCache()

    private let legacyKey = "courier.cachedNotifications"
    private let maxCount = 100

    private func key(for did: String) -> String { "courier.cachedNotifications.\(did)" }

    /// The active account's cache. Read from defaults (not AuthManager) so it
    /// is right from the first view load. Before multiple accounts there was
    /// one cache: it becomes the active account's.
    private var key: String? {
        guard let did = UserDefaults.standard.string(forKey: "courier.did") else { return nil }
        let k = key(for: did)
        let defaults = UserDefaults.standard
        if let legacy = defaults.data(forKey: legacyKey) {
            if defaults.data(forKey: k) == nil { defaults.set(legacy, forKey: k) }
            defaults.removeObject(forKey: legacyKey)
        }
        return k
    }

    func load() -> [CourierNotification] {
        guard let key, let data = UserDefaults.standard.data(forKey: key),
              let notifications = try? JSONDecoder().decode([CourierNotification].self, from: data) else {
            return []
        }
        return notifications
    }

    func save(_ notifications: [CourierNotification]) {
        let capped = Array(notifications.prefix(maxCount))
        if let key, let data = try? JSONEncoder().encode(capped) {
            UserDefaults.standard.set(data, forKey: key)
        }
    }

    /// Merge server notifications into cached ones, deduplicating by ID.
    func merge(existing: [CourierNotification], incoming: [CourierNotification]) -> [CourierNotification] {
        // The server's copy wins: it may have filled in details since.
        var index = Dictionary(existing.enumerated().map { ($1.id, $0) }, uniquingKeysWith: { first, _ in first })
        var merged = existing
        for notif in incoming {
            if let i = index[notif.id] {
                merged[i] = notif
            } else {
                index[notif.id] = merged.count
                merged.append(notif)
            }
        }
        merged.sort { $0.createdAt > $1.createdAt }
        return Array(merged.prefix(maxCount))
    }

    /// Clears the active account's cache.
    func clear() {
        if let key { UserDefaults.standard.removeObject(forKey: key) }
    }

    /// Clears an account's cache (it signed out).
    func clear(did: String) {
        UserDefaults.standard.removeObject(forKey: key(for: did))
    }
}

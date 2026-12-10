import Foundation

/// One of the account's devices, from GET /devices.
struct DeviceInfo: Codable, Identifiable, Equatable {
    let id: String
    var name: String? = nil
    let platform: String
    /// Whether it can get pushes now (it has a token).
    let canPush: Bool
    let addedAt: Int64
    let lastSeen: Int64
    /// Last expanded a notification or tapped one of its actions.
    var activeAt: Int64? = nil
    /// The device asking: this one.
    let current: Bool

    var displayName: String {
        if let name, !name.isEmpty { return name }
        switch platform {
        case "ios": return "iPhone or iPad"
        case "android", "unifiedpush": return "Android"
        default: return "Device"
        }
    }

    var symbol: String {
        let n = (name ?? "").lowercased()
        if n.contains("mac") || n.contains("desktop") { return "desktopcomputer" }
        switch platform {
        case "ios": return n.contains("ipad") ? "ipad" : "iphone"
        case "android", "unifiedpush": return "candybarphone"
        case "web": return "globe"
        default: return "iphone"
        }
    }

    /// The latest sign of use: registering, or using a notification.
    var lastSeenDate: Date { Date(timeIntervalSince1970: TimeInterval(max(lastSeen, activeAt ?? 0))) }
}

struct DeviceList: Codable {
    let devices: [DeviceInfo]
    let max: Int
}

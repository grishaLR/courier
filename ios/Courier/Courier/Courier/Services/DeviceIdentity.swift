import Foundation
import Security

/// Who this install is to the server: every request carries its ID, so the
/// account's pushes reach each of its devices and signing out removes only
/// this one.
enum DeviceIdentity {
    private static let account = "courier.installID"
    private static let lock = NSLock()
    private static var cached: String?

    /// This install's ID, made the first time it's needed. Kept in the
    /// Keychain as this-device-only, so a backup restored onto another phone
    /// doesn't bring it along (two phones with one ID would take each
    /// other's pushes). Nil before the first unlock after a reboot, when the
    /// Keychain can't be read: the request then goes without it and the
    /// server knows the device by its session, rather than a second ID
    /// being made.
    static var id: String? {
        lock.lock()
        defer { lock.unlock() }
        if let cached { return cached }
        switch read() {
        case .found(let id):
            cached = id
        case .missing:
            let id = UUID().uuidString
            if write(id) { cached = id }
        case .unreadable:
            return nil
        }
        return cached
    }

    private enum Lookup { case found(String), missing, unreadable }

    private static func read() -> Lookup {
        let query: [CFString: Any] = [
            kSecClass: kSecClassGenericPassword,
            kSecAttrAccount: account,
            kSecReturnData: true,
            kSecMatchLimit: kSecMatchLimitOne,
        ]
        var result: AnyObject?
        switch SecItemCopyMatching(query as CFDictionary, &result) {
        case errSecSuccess:
            if let data = result as? Data, let id = String(data: data, encoding: .utf8), !id.isEmpty {
                return .found(id)
            }
            return .missing
        case errSecItemNotFound:
            return .missing
        default:
            return .unreadable
        }
    }

    private static func write(_ id: String) -> Bool {
        let attrs: [CFString: Any] = [
            kSecClass: kSecClassGenericPassword,
            kSecAttrAccount: account,
            kSecValueData: Data(id.utf8),
            kSecAttrAccessible: kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly,
        ]
        return SecItemAdd(attrs as CFDictionary, nil) == errSecSuccess
    }

    /// What "Your devices" calls this one: "iPhone", "iPad", or the
    /// simulator's device ("iPhone 17 Simulator").
    static let name: String = {
        #if targetEnvironment(simulator)
        let model = ProcessInfo.processInfo.environment["SIMULATOR_DEVICE_NAME"] ?? "iOS"
        return "\(model) Simulator"
        #else
        // The hardware ID ("iPhone17,1") without its version: the family.
        var info = utsname()
        uname(&info)
        let machine = withUnsafeBytes(of: &info.machine) { raw in
            String(decoding: raw.prefix { $0 != 0 }, as: UTF8.self)
        }
        let family = machine.prefix { $0.isLetter }
        return family.isEmpty ? "iPhone" : String(family)
        #endif
    }()
}

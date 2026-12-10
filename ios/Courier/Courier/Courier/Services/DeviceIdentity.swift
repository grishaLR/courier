import Foundation

/// Who this install is to the server: every request carries its ID, so the
/// account's pushes reach each of its devices and signing out removes only
/// this one.
enum DeviceIdentity {
    /// Made once per install. Kept in UserDefaults rather than the Keychain:
    /// it must be readable on a locked phone (a token refresh in the
    /// background), and a reinstall that keeps its push token is matched to
    /// its old entry by the server anyway.
    static let id: String = {
        let key = "courier.installID"
        if let id = UserDefaults.standard.string(forKey: key), !id.isEmpty { return id }
        let id = UUID().uuidString
        UserDefaults.standard.set(id, forKey: key)
        return id
    }()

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

import Foundation
import UIKit
import UserNotifications

@MainActor
final class PushManager: NSObject, ObservableObject {
    static let shared = PushManager()

    @Published var deviceToken: String?
    @Published var permissionGranted = false

    private override init() {
        super.init()
    }

    func requestPermission() async {
        let center = UNUserNotificationCenter.current()
        do {
            let granted = try await center.requestAuthorization(options: [.alert, .badge, .sound])
            permissionGranted = granted
            if granted {
                UIApplication.shared.registerForRemoteNotifications()
            }
        } catch {
        }
    }

    func didRegisterForRemoteNotifications(deviceToken: Data) {
        let token = deviceToken.map { String(format: "%02x", $0) }.joined()
        let oldToken = self.deviceToken
        self.deviceToken = token

        // If token changed and user is logged in, update the backend
        if token != oldToken {
            Task {
                guard UserDefaults.standard.string(forKey: "courier.did") != nil else { return }
                try? await APIClient.shared.updateDeviceToken(token: token)
            }
        }
    }

    func didFailToRegisterForRemoteNotifications(error: Error) {
    }

    // MARK: - Sign-out

    private let pendingReleaseKey = "courier.pendingTokenRelease"

    /// Asks the server to stop pushing to `token`. If that fails too (offline),
    /// remembers the token and tries again on the next launch.
    func releaseToken(_ token: String) async {
        do {
            try await APIClient.shared.releaseDeviceToken(token)
            UserDefaults.standard.removeObject(forKey: pendingReleaseKey)
        } catch {
            UserDefaults.standard.set(token, forKey: pendingReleaseKey)
        }
    }

    /// Retries a release that failed at sign-out. Skipped once the user has
    /// signed in again: the token is theirs again and must keep working.
    func retryPendingRelease() async {
        guard let token = UserDefaults.standard.string(forKey: pendingReleaseKey) else { return }
        guard UserDefaults.standard.string(forKey: "courier.did") == nil else {
            UserDefaults.standard.removeObject(forKey: pendingReleaseKey)
            return
        }
        await releaseToken(token)
    }

    /// Signing in again cancels any release still pending for this device.
    func cancelPendingRelease() {
        UserDefaults.standard.removeObject(forKey: pendingReleaseKey)
    }
}

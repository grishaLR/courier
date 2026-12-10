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

        // If the token changed, update it for every signed-in account.
        if token != oldToken {
            inOrder {
                let on = await APIClient.notificationsOn()
                if await AuthManager.shared.updateDeviceTokenForAllAccounts(token, notificationsOn: on) {
                    self.reportedNotificationsOn = on
                }
            }
        }
    }

    /// Reports run one at a time, in order, so the last one sent is the
    /// one saved.
    private var lastReport: Task<Void, Never>?

    private func inOrder(_ work: @escaping @MainActor () async -> Void) {
        let previous = lastReport
        lastReport = Task { @MainActor in
            await previous?.value
            await work()
        }
    }

    private let reportedKey = "courier.reportedNotificationsOn"

    /// The notification setting last sent to the server.
    private var reportedNotificationsOn: Bool? {
        get { UserDefaults.standard.object(forKey: reportedKey) as? Bool }
        set { UserDefaults.standard.set(newValue, forKey: reportedKey) }
    }

    /// Tells the server when notifications were turned on or off in
    /// Settings since it last heard (the app is opened again after).
    /// Saved as reported only once every account has it: a failure (offline,
    /// a server error) is tried again the next time the app comes back.
    func reportNotificationSettingIfChanged() {
        inOrder {
            guard let on = await APIClient.notificationsOn(), on != self.reportedNotificationsOn else { return }
            if await AuthManager.shared.reportNotificationsForAllAccounts(on: on) {
                self.reportedNotificationsOn = on
            }
        }
    }

    func didFailToRegisterForRemoteNotifications(error: Error) {
    }

    // MARK: - Sign-out

    /// A release that failed at sign-out, retried at launch.
    private struct PendingRelease: Codable, Equatable {
        let token: String
        /// The account signed out; nil for a release from before
        /// multiple accounts (all accounts on the device).
        let did: String?
    }

    private let pendingReleasesKey = "courier.pendingTokenReleases"
    private let legacyPendingReleaseKey = "courier.pendingTokenRelease"

    private var pendingReleases: [PendingRelease] {
        get {
            var list: [PendingRelease] = []
            if let data = UserDefaults.standard.data(forKey: pendingReleasesKey),
               let saved = try? JSONDecoder().decode([PendingRelease].self, from: data) {
                list = saved
            }
            if let legacy = UserDefaults.standard.string(forKey: legacyPendingReleaseKey) {
                list.append(PendingRelease(token: legacy, did: nil))
            }
            return list
        }
        set {
            UserDefaults.standard.removeObject(forKey: legacyPendingReleaseKey)
            if newValue.isEmpty {
                UserDefaults.standard.removeObject(forKey: pendingReleasesKey)
            } else if let data = try? JSONEncoder().encode(newValue) {
                UserDefaults.standard.set(data, forKey: pendingReleasesKey)
            }
        }
    }

    /// Asks the server to stop pushing to `token` for the account `did`. If
    /// that fails too (offline), remembers it and tries again on the next
    /// launch.
    func releaseToken(_ token: String, did: String) async {
        let release = PendingRelease(token: token, did: did)
        if (try? await APIClient.shared.releaseDeviceToken(token, did: did)) != nil {
            pendingReleases.removeAll { $0 == release }
        } else if !pendingReleases.contains(release) {
            pendingReleases.append(release)
        }
    }

    /// Retries releases that failed at sign-out. One for an account that has
    /// signed in again is dropped: its pushes must keep working.
    func retryPendingRelease() async {
        let signedIn = Set(AuthManager.shared.accounts.map(\.did))
        var remaining: [PendingRelease] = []
        for release in pendingReleases {
            if let did = release.did {
                if signedIn.contains(did) { continue }
            } else if !signedIn.isEmpty {
                continue // from before multiple accounts: someone is signed in again
            }
            if (try? await APIClient.shared.releaseDeviceToken(release.token, did: release.did)) == nil {
                remaining.append(release)
            }
        }
        pendingReleases = remaining
    }

    /// Signing in to an account cancels any release still pending for it.
    func cancelPendingRelease(did: String) {
        pendingReleases.removeAll { $0.did == did || $0.did == nil }
    }
}

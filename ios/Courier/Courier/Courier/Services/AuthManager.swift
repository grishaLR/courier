import Foundation
import UIKit

/// A signed-in account. Its Courier session token lives in the Keychain.
struct Account: Codable, Identifiable, Equatable {
    let did: String
    var handle: String
    /// Bluesky profile picture, refreshed from the profile on launch.
    var avatar: String?

    var id: String { did }

    var avatarURL: URL? { avatar.flatMap(URL.init(string:)) }
}

/// The accounts signed in on this phone, Bluesky-app style: each keeps its
/// own Courier session, and pushes arrive for all of them. One is active:
/// the inbox, preferences and live stream show that one.
@MainActor
final class AuthManager: ObservableObject {
    static let shared = AuthManager()

    @Published private(set) var accounts: [Account] = []
    @Published var isAuthenticated = false
    /// The active account.
    @Published var did: String?
    @Published var handle: String?

    /// The active account, for views that need more than its DID.
    var activeAccount: Account? { accounts.first { $0.did == did } }

    private(set) var sessionToken: String?
    private let defaults = UserDefaults.standard
    private let oauthService = OAuthService.shared

    // "courier.did" holds the active account (as it did when there was only
    // one), so code that only needs "is anyone signed in" keeps working.
    private let activeKey = "courier.did"
    private let accountsKey = "courier.accounts"

    private func tokenKey(_ did: String) -> String { "courier.sessionToken.\(did)" }

    private init() {
        migrateSingleAccount()
        if let data = defaults.data(forKey: accountsKey),
           let saved = try? JSONDecoder().decode([Account].self, from: data) {
            // Drop any account whose session went missing; one that can't
            // be read yet (a launch while the phone is locked) stays.
            accounts = saved.filter { KeychainHelper.presence(forKey: tokenKey($0.did)) != .missing }
        }
        let active = accounts.first { $0.did == defaults.string(forKey: activeKey) } ?? accounts.first
        activate(active)
        Task { await refreshProfiles() }
        // Started while locked: the session is readable once it's unlocked.
        NotificationCenter.default.addObserver(
            forName: UIApplication.protectedDataDidBecomeAvailableNotification, object: nil, queue: .main
        ) { _ in
            Task { @MainActor in AuthManager.shared.reloadSessionAfterUnlock() }
        }
    }

    private func reloadSessionAfterUnlock() {
        guard sessionToken == nil, let account = activeAccount ?? accounts.first else { return }
        activate(account)
    }

    /// Updates each account's handle and avatar from its profile. Failures
    /// keep what was saved: the avatar is decoration.
    func refreshProfiles() async {
        for account in accounts {
            guard let profile = await ProfileService.fetch(did: account.did),
                  let i = accounts.firstIndex(where: { $0.did == account.did }) else { continue }
            var updated = accounts[i]
            updated.avatar = profile.avatar ?? updated.avatar
            if let h = profile.handle, h != "handle.invalid" { updated.handle = h }
            guard updated != accounts[i] else { continue }
            accounts[i] = updated
            if updated.did == did { handle = updated.handle }
        }
        saveAccounts()
    }

    /// Before multiple accounts, the one session was stored under fixed keys.
    private func migrateSingleAccount() {
        guard defaults.data(forKey: accountsKey) == nil,
              let did = defaults.string(forKey: activeKey),
              let token = KeychainHelper.load(forKey: "courier.sessionToken") else { return }
        let account = Account(did: did, handle: defaults.string(forKey: "courier.handle") ?? did)
        KeychainHelper.save(token, forKey: tokenKey(did))
        if let data = try? JSONEncoder().encode([account]) {
            defaults.set(data, forKey: accountsKey)
        }
        KeychainHelper.delete(forKey: "courier.sessionToken")
        defaults.removeObject(forKey: "courier.handle")
    }

    private func saveAccounts() {
        if let data = try? JSONEncoder().encode(accounts) {
            defaults.set(data, forKey: accountsKey)
        }
    }

    /// Makes `account` the active one (nil: signed out of everything).
    private func activate(_ account: Account?) {
        ThreadFollows.shared.clear()
        did = account?.did
        handle = account?.handle
        sessionToken = account.flatMap { KeychainHelper.load(forKey: tokenKey($0.did)) }
        if let account {
            defaults.set(account.did, forKey: activeKey)
        } else {
            defaults.removeObject(forKey: activeKey)
        }
        isAuthenticated = did != nil && sessionToken != nil
        let token = sessionToken
        Task { await APIClient.shared.setSessionToken(token) }
    }

    /// Signs in, or adds another account when already signed in. The new
    /// account becomes the active one.
    func authenticate(handleOrDID: String) async throws {
        let inputHandle = handleOrDID.starts(with: "did:") ? nil : handleOrDID

        // Server-side OAuth: returns session token + authenticated DID
        let result = try await oauthService.authenticate(handleOrDID: handleOrDID)
        let resolvedHandle = inputHandle ?? result.did

        KeychainHelper.save(result.sessionToken, forKey: tokenKey(result.did))
        let account = Account(did: result.did, handle: resolvedHandle)
        if let i = accounts.firstIndex(where: { $0.did == result.did }) {
            accounts[i] = account // signed in again to the same account
        } else {
            accounts.append(account)
        }
        saveAccounts()
        PushManager.shared.cancelPendingRelease(did: result.did)

        await APIClient.shared.setSessionToken(result.sessionToken)
        activate(account)
        Task { await refreshProfiles() }

        // Register the device for this account with its own session.
        if let token = PushManager.shared.deviceToken {
            _ = try await APIClient.shared.register(
                handle: resolvedHandle,
                did: result.did,
                deviceToken: token,
                sessionToken: result.sessionToken
            )
        }
    }

    /// Switches the inbox, preferences and live stream to another account.
    func switchTo(did: String) async {
        guard did != self.did, let account = accounts.first(where: { $0.did == did }) else { return }
        // Point the API client at the new session before views reload.
        await APIClient.shared.setSessionToken(KeychainHelper.load(forKey: tokenKey(did)))
        activate(account)
    }

    /// The session of a signed-in account, for work on its behalf (a
    /// notification action) whichever account is active. Nil if it isn't
    /// signed in here, or the Keychain can't be read yet.
    func session(for did: String) -> String? {
        guard accounts.contains(where: { $0.did == did }) else { return nil }
        return KeychainHelper.load(forKey: tokenKey(did))
    }

    /// Sends a new device token to the server for every account.
    /// True only if every signed-in account got it.
    @discardableResult
    func updateDeviceTokenForAllAccounts(_ token: String, notificationsOn: Bool?) async -> Bool {
        await forAllAccounts { session in
            try await APIClient.shared.updateDeviceToken(token: token, sessionToken: session, notificationsOn: notificationsOn)
        }
    }

    /// Reports the notification setting for every account. True only if
    /// every signed-in account got it.
    func reportNotificationsForAllAccounts(on: Bool) async -> Bool {
        await forAllAccounts { session in
            try await APIClient.shared.setNotifications(on: on, sessionToken: session)
        }
    }

    /// Runs send for every account's session, whatever the others do:
    /// true if there was at least one account and none is left to retry.
    /// An account whose session the server refuses (401/403, signed out
    /// or expired) is done: retrying it can't work.
    private func forAllAccounts(_ send: (String) async throws -> Void) async -> Bool {
        guard !accounts.isEmpty else { return false }
        var retry = false
        for account in accounts {
            // Unreadable (a launch before the first unlock): not sent, so
            // try again, rather than count it as done.
            guard let session = KeychainHelper.load(forKey: tokenKey(account.did)) else {
                retry = true
                continue
            }
            do {
                try await send(session)
            } catch APIError.httpError(let code) where code == 401 || code == 403 {
                continue
            } catch {
                retry = true
            }
        }
        return !retry
    }

    /// Signs out of the active account only. Another signed-in account, if
    /// any, becomes active.
    func signOut() async {
        guard let did else { return }
        // Unregister deletes this account's data and stops its pushes. If it
        // fails (expired session, no network), release the device token for
        // this account so a signed-out account doesn't keep notifying.
        let unregistered = (try? await APIClient.shared.unregister(did: did)) != nil
        if !unregistered, let token = PushManager.shared.deviceToken {
            await PushManager.shared.releaseToken(token, did: did)
        }
        await forgetLocally(did)
    }

    /// Deletes everything Courier keeps for the active account, on every
    /// device, then signs out of it here. Throws, leaving the account signed
    /// in, when the server couldn't delete it: nothing is pretended gone.
    func deleteAccountData() async throws {
        guard let did else { return }
        try await APIClient.shared.deleteAccount(did: did)
        await forgetLocally(did)
    }

    /// Drops the account from this phone: its session, cached inbox and
    /// place in the account list. Another signed-in account becomes active.
    private func forgetLocally(_ did: String) async {
        KeychainHelper.delete(forKey: tokenKey(did))
        await NotificationCache.shared.clear(did: did)
        accounts.removeAll { $0.did == did }
        saveAccounts()
        let next = accounts.first
        await APIClient.shared.setSessionToken(next.flatMap { KeychainHelper.load(forKey: tokenKey($0.did)) })
        activate(next)
    }
}

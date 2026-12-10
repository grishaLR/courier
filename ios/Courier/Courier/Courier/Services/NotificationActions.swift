import Foundation
import UIKit
import UserNotifications

/// The buttons under an expanded notification (long-press), and what tapping
/// a notification or one of them does. Every one of them counts as using
/// Courier on this device (shown in Your Devices).
///
/// The server's push category is the notification's type, plus "sweep" and
/// "sweepApprove" for the admins' stale-sweep report.
@MainActor
enum NotificationActions {
    static let open = "courier.open"
    static let inbox = "courier.inbox"
    static let muteThread = "courier.muteThread"
    static let sweepRemove = "courier.sweepRemove"

    static func register() {
        let openAction = UNNotificationAction(identifier: open, title: "Open", options: [.foreground],
                                              icon: UNNotificationActionIcon(systemImageName: "arrow.up.forward.app"))
        let inboxAction = UNNotificationAction(identifier: inbox, title: "See in Courier", options: [.foreground],
                                               icon: UNNotificationActionIcon(systemImageName: "tray"))
        // Unlock first: the session can't be read on a locked phone.
        let muteAction = UNNotificationAction(identifier: muteThread, title: "Mute thread", options: [.destructive, .authenticationRequired],
                                              icon: UNNotificationActionIcon(systemImageName: "bell.slash"))
        let removeAction = UNNotificationAction(identifier: sweepRemove, title: "Remove", options: [.destructive, .authenticationRequired],
                                                icon: UNNotificationActionIcon(systemImageName: "trash"))
        var categories = Set<UNNotificationCategory>()
        for type in NotificationType.allCases where type != .unknown {
            let actions: [UNNotificationAction]
            switch type {
            case .generic: actions = [inboxAction] // a summary: nothing to open
            case .thread: actions = [openAction, muteAction, inboxAction]
            default: actions = [openAction, inboxAction]
            }
            categories.insert(UNNotificationCategory(identifier: type.rawValue, actions: actions, intentIdentifiers: []))
        }
        categories.insert(UNNotificationCategory(identifier: "sweep", actions: [], intentIdentifiers: []))
        categories.insert(UNNotificationCategory(identifier: "sweepApprove", actions: [removeAction], intentIdentifiers: []))
        UNUserNotificationCenter.current().setNotificationCategories(categories)
    }

    static func handle(_ response: UNNotificationResponse) async {
        let info = response.notification.request.content.userInfo
        let forDid = info["forDid"] as? String ?? ""
        switch response.actionIdentifier {
        case UNNotificationDismissActionIdentifier:
            return
        case muteThread:
            await mute(info, forDid: forDid)
        case sweepRemove:
            await approve(info, forDid: forDid)
        case inbox:
            if !forDid.isEmpty { await AuthManager.shared.switchTo(did: forDid) }
        default:
            // A tap on the notification, or Open.
            await openTarget(info, forDid: forDid)
        }
        await markActive(forDid: forDid)
    }

    /// Prefers the server's deep link (the person's app) over the raw AT URI.
    private static func openTarget(_ info: [AnyHashable: Any], forDid: String) async {
        // A push for another account on this phone: show that account's
        // inbox when the user comes back to Courier.
        if !forDid.isEmpty {
            await AuthManager.shared.switchTo(did: forDid)
        }
        if let deepLink = info["deepLink"] as? String, !deepLink.isEmpty, let url = URL(string: deepLink) {
            await UIApplication.shared.open(url)
        } else if let uri = info["uri"] as? String, !uri.isEmpty {
            DeepLinkHandler.open(atURI: uri)
        } else if let root = info["threadRoot"] as? String, !root.isEmpty {
            // A thread's summary: the thread.
            DeepLinkHandler.open(atURI: root)
        }
    }

    private static func mute(_ info: [AnyHashable: Any], forDid: String) async {
        guard let root = info["threadRoot"] as? String ?? info["uri"] as? String,
              let session = AuthManager.shared.session(for: forDid) else {
            await tell("Couldn't mute the thread", "Open Courier and mute it from the inbox.")
            return
        }
        do {
            let silenced = try await APIClient.shared.silenceThread(uri: root, sessionToken: session)
            if forDid == AuthManager.shared.did {
                ThreadFollows.shared.silenced(root: silenced)
            }
        } catch APIError.httpError(401) {
            await tell("Couldn't mute the thread", "Your session expired. Open Courier and sign in again.")
        } catch APIError.httpError(404) {
            await tell("Couldn't mute the thread", "That thread is gone.")
        } catch {
            await tell("Couldn't mute the thread", "Open Courier and mute it from the inbox.")
        }
    }

    /// Remove on the sweep report: the server does what that report listed,
    /// and its own push says what was done.
    private static func approve(_ info: [AnyHashable: Any], forDid: String) async {
        guard let sig = info["sweepSig"] as? String,
              let session = AuthManager.shared.session(for: forDid) else {
            await tell("Courier sweep", "Couldn't approve: sign in to the admin account on this phone.")
            return
        }
        do {
            _ = try await APIClient.shared.approveSweep(sig: sig, sessionToken: session)
        } catch APIError.httpError(409) {
            await tell("Courier sweep", "Nothing removed: the report changed since. The latest report has what's waiting.")
        } catch APIError.httpError(403) {
            await tell("Courier sweep", "Only an admin account can approve the sweep.")
        } catch APIError.httpError(401) {
            await tell("Courier sweep", "Your session expired. Open Courier and sign in again.")
        } catch {
            await tell("Courier sweep", "Couldn't reach Courier. Try again from the report.")
        }
    }

    private static func markActive(forDid: String) async {
        guard let session = AuthManager.shared.session(for: forDid) else { return }
        try? await APIClient.shared.markActive(sessionToken: session)
    }

    /// A local notification: the result of an action done in the background.
    private static func tell(_ title: String, _ body: String) async {
        let content = UNMutableNotificationContent()
        content.title = title
        content.body = body
        try? await UNUserNotificationCenter.current().add(
            UNNotificationRequest(identifier: UUID().uuidString, content: content, trigger: nil))
    }
}

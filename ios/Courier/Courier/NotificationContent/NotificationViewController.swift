import SwiftUI
import UIKit
import UserNotifications
import UserNotificationsUI

/// The expanded notification (long-press): the post in full with what it
/// answered, or who followed. It reads the details with the signed link the
/// push carries: an extension has no session of its own.
final class NotificationViewController: UIViewController, UNNotificationContentExtension {
    private let model = ExpandedModel()
    private var host: UIHostingController<ExpandedNotificationView>?

    override func viewDidLoad() {
        super.viewDidLoad()
        let host = UIHostingController(rootView: ExpandedNotificationView(model: model))
        host.sizingOptions = .preferredContentSize
        host.view.backgroundColor = .clear
        host.view.translatesAutoresizingMaskIntoConstraints = false
        addChild(host)
        view.addSubview(host.view)
        NSLayoutConstraint.activate([
            host.view.leadingAnchor.constraint(equalTo: view.leadingAnchor),
            host.view.trailingAnchor.constraint(equalTo: view.trailingAnchor),
            host.view.topAnchor.constraint(equalTo: view.topAnchor),
            host.view.bottomAnchor.constraint(equalTo: view.bottomAnchor),
        ])
        host.didMove(toParent: self)
        self.host = host
    }

    // The view grows as the details arrive.
    override func preferredContentSizeDidChange(forChildContentContainer container: UIContentContainer) {
        super.preferredContentSizeDidChange(forChildContentContainer: container)
        preferredContentSize = CGSize(width: view.bounds.width, height: container.preferredContentSize.height)
    }

    func didReceive(_ notification: UNNotification) {
        model.load(notification.request.content)
    }
}

@MainActor
final class ExpandedModel: ObservableObject {
    @Published var title = ""
    @Published var headline = ""
    /// The rest of the push's body: shown until (unless) the details come.
    @Published var preview = ""
    @Published var details: NotificationDetails?
    @Published var loading = false

    private var task: Task<Void, Never>?

    func load(_ content: UNNotificationContent) {
        // The server's own title and body ("<who> <did what>", then the
        // preview): the service extension rewrites content.title and body
        // for the avatar layout, but aps.alert keeps what was sent.
        let alert = (content.userInfo["aps"] as? [String: Any])?["alert"] as? [String: Any]
        title = alert?["title"] as? String ?? content.title
        let body = alert?["body"] as? String ?? content.body
        let lines = body.split(separator: "\n", maxSplits: 1, omittingEmptySubsequences: false)
        headline = lines.first.map(String.init) ?? ""
        preview = lines.count > 1 ? String(lines[1]) : ""
        guard let link = content.userInfo["details"] as? String, !link.isEmpty else { return }
        loading = true
        task?.cancel()
        task = Task {
            let details = await DetailsLink.fetch(link)
            guard !Task.isCancelled else { return }
            self.details = details
            self.loading = false
        }
    }
}

/// Reads a notification's details by its push's signed link.
enum DetailsLink {
    #if DEBUG
    static let base = URL(string: "http://localhost:8080")!
    #else
    static let base = URL(string: "https://api.courier.social")!
    #endif

    static func fetch(_ link: String) async -> NotificationDetails? {
        var req = URLRequest(url: base.appendingPathComponent("notifications/details/link"), timeoutInterval: 8)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        // expanded: someone long-pressed it, which counts as using Courier
        // on this phone.
        req.httpBody = try? JSONSerialization.data(withJSONObject: ["t": link, "expanded": true])
        guard let (data, response) = try? await URLSession.shared.data(for: req),
              (response as? HTTPURLResponse)?.statusCode == 200 else { return nil }
        return try? JSONDecoder().decode(NotificationDetails.self, from: data)
    }
}

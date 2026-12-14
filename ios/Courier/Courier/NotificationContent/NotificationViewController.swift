import Combine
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
    private var hostHeight: NSLayoutConstraint?
    private var changes: AnyCancellable?

    override func viewDidLoad() {
        super.viewDidLoad()
        let host = UIHostingController(rootView: ExpandedNotificationView(model: model))
        host.view.backgroundColor = .clear
        host.view.translatesAutoresizingMaskIntoConstraints = false
        addChild(host)
        view.addSubview(host.view)
        // Pinned to the top, at its own height: when iOS allows less room
        // than it needs, the bottom is cut, never the header.
        view.clipsToBounds = true
        let height = host.view.heightAnchor.constraint(equalToConstant: 0)
        NSLayoutConstraint.activate([
            host.view.leadingAnchor.constraint(equalTo: view.leadingAnchor),
            host.view.trailingAnchor.constraint(equalTo: view.trailingAnchor),
            host.view.topAnchor.constraint(equalTo: view.topAnchor),
            height,
        ])
        host.didMove(toParent: self)
        self.host = host
        hostHeight = height
        // The view grows as the details arrive: measure once SwiftUI has
        // the change (objectWillChange fires before it).
        changes = model.objectWillChange.sink { [weak self] _ in
            DispatchQueue.main.async { self?.resize() }
        }
    }

    override func viewDidLayoutSubviews() {
        super.viewDidLayoutSubviews()
        resize()
    }

    /// Measures the content at the view's real width. SwiftUI's own ideal
    /// size assumes unlimited width (each paragraph one line), which came
    /// out too short and cut wrapped text at both ends.
    private func resize() {
        guard let host, let hostHeight else { return }
        let width = view.bounds.width
        guard width > 0 else { return }
        let fit = host.sizeThatFits(in: CGSize(width: width, height: .greatestFiniteMagnitude))
        let height = ceil(fit.height)
        if hostHeight.constant != height { hostHeight.constant = height }
        let size = CGSize(width: width, height: height)
        if preferredContentSize != size { preferredContentSize = size }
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
    /// Who it's from and in which app, as the banner showed them.
    @Published var avatar: URL?
    @Published var badge: URL?
    @Published var source = ""
    /// The notification's own picture (a status's bufo), shown as a sticker.
    @Published var picture: URL?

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

        let info = content.userInfo
        func text(_ key: String) -> String { info[key] as? String ?? "" }
        func url(_ key: String) -> URL? { URL(string: text(key)).flatMap { $0.scheme == nil ? nil : $0 } }
        avatar = url("fromAvatar")
        badge = url("appFavicon")
        // As the banner: the app, then the account it reached when there
        // are several, else the sender's handle.
        let handle = text("forHandle").isEmpty ? text("fromHandle") : text("forHandle")
        source = [text("appName"), handle.isEmpty ? "" : "@" + handle]
            .filter { !$0.isEmpty }
            .joined(separator: " · ")
        picture = url("image")
        // The service extension attached the picture's own bytes (a GIF
        // plays): read them rather than downloading it again.
        if let picture, let attached = content.attachments.first(where: { $0.identifier == "picture" }) {
            let file = attached.url
            let scoped = file.startAccessingSecurityScopedResource()
            if let data = try? Data(contentsOf: file) {
                AnimatedImage.prime(picture, data: data)
            }
            if scoped { file.stopAccessingSecurityScopedResource() }
        }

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

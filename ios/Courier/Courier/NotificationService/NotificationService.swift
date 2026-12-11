import Intents
import UIKit
import UserNotifications

/// Turns each push into a Communication Notification: the sender's avatar,
/// with the source app's icon badged onto it, in place of Courier's icon.
/// iOS adds Courier's own icon as the second badge. If anything is missing
/// or fails, the notification is shown as it arrived.
class NotificationService: UNNotificationServiceExtension {
    var contentHandler: ((UNNotificationContent) -> Void)?
    var bestAttemptContent: UNMutableNotificationContent?

    override func didReceive(_ request: UNNotificationRequest, withContentHandler contentHandler: @escaping (UNNotificationContent) -> Void) {
        self.contentHandler = contentHandler
        bestAttemptContent = (request.content.mutableCopy() as? UNMutableNotificationContent)

        guard let content = bestAttemptContent else {
            contentHandler(request.content)
            return
        }

        let info = content.userInfo
        let avatarURL = Self.url(info["fromAvatar"])
        let faviconURL = Self.url(info["appFavicon"])
        // A picture standing for the notification (a status's bufo):
        // the thumbnail beside it.
        let pictureURL = Self.url(info["image"])

        var avatar: UIImage?
        var favicon: UIImage?
        var picture: Data?
        let group = DispatchGroup()
        if let avatarURL {
            group.enter()
            Self.downloadImage(url: avatarURL) { avatar = $0; group.leave() }
        }
        if let faviconURL {
            group.enter()
            Self.downloadImage(url: faviconURL) { favicon = $0; group.leave() }
        }
        if let pictureURL {
            group.enter()
            Self.downloadData(url: pictureURL) { picture = $0; group.leave() }
        }

        group.notify(queue: .main) { [weak self] in
            guard let self, self.contentHandler != nil else { return }
            if let picture, let attachment = Self.pictureAttachment(picture) {
                content.attachments = [attachment]
            }
            if let image = Self.senderImage(avatar: avatar, badge: favicon),
               let updated = self.communicationContent(content, image: image) {
                self.deliver(updated)
                return
            }
            // Fallback: the old look, the app's icon as a thumbnail.
            if content.attachments.isEmpty, let attachment = Self.attachment(for: favicon ?? avatar) {
                content.attachments = [attachment]
            }
            self.deliver(content)
        }
    }

    override func serviceExtensionTimeWillExpire() {
        if let content = bestAttemptContent {
            deliver(content)
        }
    }

    /// Calls the content handler once.
    private func deliver(_ content: UNNotificationContent) {
        guard let handler = contentHandler else { return }
        contentHandler = nil
        handler(content)
    }

    // MARK: - Communication notification

    private func communicationContent(_ original: UNMutableNotificationContent, image: UIImage) -> UNNotificationContent? {
        guard let png = image.pngData(),
              let content = original.mutableCopy() as? UNMutableNotificationContent else { return nil }
        let info = content.userInfo
        let fromDID = info["fromDid"] as? String ?? ""
        let fromHandle = info["fromHandle"] as? String ?? ""
        let appName = info["appName"] as? String ?? ""

        // The server's body is "<who> <did what>" then, optionally, a preview
        // of the post. The first line becomes the title, next to the avatar.
        let lines = content.body.split(separator: "\n", maxSplits: 1, omittingEmptySubsequences: false)
        guard let headline = lines.first.map(String.init), !headline.isEmpty else { return nil }
        let preview = lines.count > 1 ? String(lines[1]) : ""

        // With several accounts on the phone, the server names the one this
        // is for; otherwise the sender's handle.
        let forHandle = info["forHandle"] as? String ?? ""
        let shownHandle = forHandle.isEmpty ? fromHandle : forHandle
        let source = [appName, shownHandle.isEmpty ? "" : "@\(shownHandle)"]
            .filter { !$0.isEmpty }
            .joined(separator: " · ")
        content.title = headline
        if preview.isEmpty {
            content.body = source
        } else {
            // Which account it reached matters even with a preview.
            content.body = forHandle.isEmpty ? preview : "\(preview)\n\(source)"
        }

        let inImage = INImage(imageData: png)
        let sender = INPerson(
            personHandle: INPersonHandle(value: fromDID.isEmpty ? fromHandle : fromDID, type: .unknown),
            nameComponents: nil,
            displayName: headline, // iOS shows the sender's name as the title
            image: inImage,
            contactIdentifier: nil,
            customIdentifier: fromDID.isEmpty ? nil : fromDID
        )
        let intent = INSendMessageIntent(
            recipients: nil,
            outgoingMessageType: .outgoingMessageText,
            content: content.body,
            speakableGroupName: nil,
            // The server's thread (all the likes on one post), so they stack.
            conversationIdentifier: content.threadIdentifier.isEmpty
                ? (fromDID.isEmpty ? nil : fromDID)
                : content.threadIdentifier,
            serviceName: appName.isEmpty ? nil : appName,
            sender: sender,
            attachments: nil
        )
        intent.setImage(inImage, forParameterNamed: \.sender)

        let interaction = INInteraction(intent: intent, response: nil)
        interaction.direction = .incoming
        interaction.donate(completion: nil)

        return try? content.updating(from: intent)
    }

    // MARK: - Images

    /// The avatar with the app's icon in a white disc at its lower left (iOS
    /// puts Courier's icon at the lower right). Either image alone is used
    /// as is.
    static func senderImage(avatar: UIImage?, badge: UIImage?) -> UIImage? {
        guard let avatar else { return badge }
        let size: CGFloat = 256
        let format = UIGraphicsImageRendererFormat()
        format.scale = 1
        format.opaque = false
        return UIGraphicsImageRenderer(size: CGSize(width: size, height: size), format: format).image { _ in
            avatar.draw(in: aspectFill(avatar.size, in: CGRect(x: 0, y: 0, width: size, height: size)))
            guard let badge else { return }

            // iOS crops the image to a circle: keep the badge inside it.
            let radius = size * 0.17
            let offset = (size / 2 - radius) * 0.7071
            let center = CGPoint(x: size / 2 - offset, y: size / 2 + offset)
            let disc = CGRect(x: center.x - radius, y: center.y - radius, width: radius * 2, height: radius * 2)
            UIColor.white.setFill()
            UIBezierPath(ovalIn: disc).fill()

            let inner = disc.insetBy(dx: radius * 0.22, dy: radius * 0.22)
            UIBezierPath(roundedRect: inner, cornerRadius: inner.width * 0.22).addClip()
            badge.draw(in: aspectFill(badge.size, in: inner))
        }
    }

    private static func aspectFill(_ imageSize: CGSize, in rect: CGRect) -> CGRect {
        guard imageSize.width > 0, imageSize.height > 0 else { return rect }
        let scale = max(rect.width / imageSize.width, rect.height / imageSize.height)
        let w = imageSize.width * scale, h = imageSize.height * scale
        return CGRect(x: rect.midX - w / 2, y: rect.midY - h / 2, width: w, height: h)
    }

    private static func url(_ value: Any?) -> URL? {
        guard let s = value as? String, !s.isEmpty else { return nil }
        return URL(string: s)
    }

    private static let urlSession: URLSession = {
        let config = URLSessionConfiguration.default
        config.timeoutIntervalForRequest = 8
        config.timeoutIntervalForResource = 12
        return URLSession(configuration: config)
    }()

    private static func downloadImage(url: URL, completion: @escaping (UIImage?) -> Void) {
        downloadData(url: url) { completion($0.flatMap(UIImage.init(data:))) }
    }

    private static func downloadData(url: URL, completion: @escaping (Data?) -> Void) {
        urlSession.dataTask(with: url) { data, _, error in
            completion(error == nil ? data : nil)
        }.resume()
    }

    /// The notification's picture: a GIF (a bufo) kept as it is, so the
    /// expanded notification plays it without fetching it again; anything
    /// else as a JPEG.
    private static func pictureAttachment(_ data: Data) -> UNNotificationAttachment? {
        guard data.starts(with: Array("GIF8".utf8)) else {
            return attachment(for: UIImage(data: data), identifier: "picture")
        }
        let url = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString + ".gif")
        do {
            try data.write(to: url)
            return try UNNotificationAttachment(identifier: "picture", url: url, options: nil)
        } catch {
            return attachment(for: UIImage(data: data), identifier: "picture")
        }
    }

    /// A JPEG copy of the image as an attachment (notifications don't
    /// support WebP, which many avatars are).
    private static func attachment(for image: UIImage?, identifier: String = "media") -> UNNotificationAttachment? {
        guard let image, let jpeg = image.jpegData(compressionQuality: 0.8) else { return nil }
        let url = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString + ".jpg")
        do {
            try jpeg.write(to: url)
            return try UNNotificationAttachment(identifier: identifier, url: url, options: nil)
        } catch {
            return nil
        }
    }
}

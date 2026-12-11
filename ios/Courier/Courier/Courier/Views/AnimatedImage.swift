import SwiftUI
import UIKit
import ImageIO

/// A remote image that plays when it's animated (a status's bufo GIF), shrunk
/// to the size it's shown at. With Reduce Motion on, its first frame stays.
struct AnimatedImage: View {
    let url: URL
    /// The longest side it's drawn at, in points.
    let size: CGFloat
    /// Fills its frame, cropped (an avatar), instead of fitting inside it.
    var fill = false

    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    @Environment(\.displayScale) private var scale
    @State private var image: UIImage?

    var body: some View {
        Group {
            if let image {
                AnimatedImageView(image: image, fill: fill)
            } else {
                Color.clear
            }
        }
        .task(id: "\(url.absoluteString)|\(reduceMotion)") {
            image = await AnimatedImage.load(url, maxPixels: size * scale, still: reduceMotion)
        }
    }

    /// Frames decoded once per URL and size, kept while memory allows.
    private static let cache = NSCache<NSString, UIImage>()

    /// Bytes already on the phone, by URL: what a push brought with it,
    /// so the expanded notification needn't download it again.
    private static let primed = NSCache<NSString, NSData>()

    /// Gives the bytes behind url, so loading it reads them instead.
    static func prime(_ url: URL, data: Data) {
        primed.setObject(data as NSData, forKey: url.absoluteString as NSString)
    }

    static func load(_ url: URL, maxPixels: CGFloat, still: Bool) async -> UIImage? {
        let key = "\(url.absoluteString)|\(Int(maxPixels))|\(still)" as NSString
        if let hit = cache.object(forKey: key) { return hit }
        let data: Data
        if let local = primed.object(forKey: url.absoluteString as NSString) {
            data = local as Data
        } else {
            guard let (fetched, _) = try? await URLSession.shared.data(from: url) else { return nil }
            data = fetched
        }
        let decoded = await Task.detached(priority: .utility) {
            decode(data, maxPixels: maxPixels, still: still)
        }.value
        if let decoded { cache.setObject(decoded, forKey: key) }
        return decoded
    }

    /// Every frame (or just the first, when still), downsampled, with the
    /// GIF's own timing.
    nonisolated static func decode(_ data: Data, maxPixels: CGFloat, still: Bool) -> UIImage? {
        guard let source = CGImageSourceCreateWithData(data as CFData, nil) else { return nil }
        let count = still ? min(1, CGImageSourceGetCount(source)) : CGImageSourceGetCount(source)
        let options: [CFString: Any] = [
            kCGImageSourceCreateThumbnailFromImageAlways: true,
            kCGImageSourceCreateThumbnailWithTransform: true,
            kCGImageSourceThumbnailMaxPixelSize: max(1, Int(maxPixels)),
        ]
        var frames: [UIImage] = []
        var duration: TimeInterval = 0
        for i in 0..<count {
            guard let cg = CGImageSourceCreateThumbnailAtIndex(source, i, options as CFDictionary) else { continue }
            frames.append(UIImage(cgImage: cg))
            duration += frameDelay(source, at: i)
        }
        guard let first = frames.first else { return nil }
        if frames.count == 1 { return first }
        return UIImage.animatedImage(with: frames, duration: duration) ?? first
    }

    /// A frame's delay; browsers treat very short ones as 0.1s, and so do we.
    nonisolated private static func frameDelay(_ source: CGImageSource, at i: Int) -> TimeInterval {
        let props = CGImageSourceCopyPropertiesAtIndex(source, i, nil) as? [CFString: Any]
        let gif = props?[kCGImagePropertyGIFDictionary] as? [CFString: Any]
        let delay = (gif?[kCGImagePropertyGIFUnclampedDelayTime] as? Double)
            ?? (gif?[kCGImagePropertyGIFDelayTime] as? Double) ?? 0.1
        return delay < 0.02 ? 0.1 : delay
    }
}

/// UIImageView plays a UIImage's frames; SwiftUI's Image shows only one.
private struct AnimatedImageView: UIViewRepresentable {
    let image: UIImage
    let fill: Bool

    func makeUIView(context: Context) -> UIImageView {
        let view = UIImageView()
        view.contentMode = fill ? .scaleAspectFill : .scaleAspectFit
        view.clipsToBounds = true
        view.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)
        view.setContentCompressionResistancePriority(.defaultLow, for: .vertical)
        return view
    }

    func updateUIView(_ view: UIImageView, context: Context) {
        if view.image !== image { view.image = image }
    }
}

/// A picture standing for the notification (a status's bufo) as itself, a
/// sticker: whole and near its own size, not stretched across a photo tile.
struct StickerImage: View {
    let url: URL
    var side: CGFloat = 112

    var body: some View {
        AnimatedImage(url: url, size: side)
            .frame(width: side, height: side)
    }
}

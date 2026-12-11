import SwiftUI
import UIKit
import ImageIO

/// A remote image that plays when it's animated (a status's bufo GIF), shrunk
/// to the size it's shown at. With Reduce Motion on, its first frame stays.
struct AnimatedImage: View {
    let url: URL
    /// The longest side it's drawn at, in points.
    let size: CGFloat

    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    @Environment(\.displayScale) private var scale
    @State private var image: UIImage?

    var body: some View {
        Group {
            if let image {
                AnimatedImageView(image: image)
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

    static func load(_ url: URL, maxPixels: CGFloat, still: Bool) async -> UIImage? {
        let key = "\(url.absoluteString)|\(Int(maxPixels))|\(still)" as NSString
        if let hit = cache.object(forKey: key) { return hit }
        guard let (data, _) = try? await URLSession.shared.data(from: url) else { return nil }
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

    func makeUIView(context: Context) -> UIImageView {
        let view = UIImageView()
        view.contentMode = .scaleAspectFit
        view.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)
        view.setContentCompressionResistancePriority(.defaultLow, for: .vertical)
        return view
    }

    func updateUIView(_ view: UIImageView, context: Context) {
        if view.image !== image { view.image = image }
    }
}

import Foundation
import ImageIO
import Testing
import UIKit
import UniformTypeIdentifiers
@testable import Courier

struct AnimatedImageTests {

    /// A two-frame 64×64 GIF, 0.2s a frame.
    private func gif() throws -> Data {
        let data = NSMutableData()
        let dest = try #require(CGImageDestinationCreateWithData(data, UTType.gif.identifier as CFString, 2, nil))
        for color in [UIColor.red, UIColor.blue] {
            let frame = UIGraphicsImageRenderer(size: CGSize(width: 64, height: 64), format: {
                let f = UIGraphicsImageRendererFormat(); f.scale = 1; return f
            }()).image { ctx in color.setFill(); ctx.fill(CGRect(x: 0, y: 0, width: 64, height: 64)) }
            let props = [kCGImagePropertyGIFDictionary: [kCGImagePropertyGIFDelayTime: 0.2]] as CFDictionary
            CGImageDestinationAddImage(dest, try #require(frame.cgImage), props)
        }
        #expect(CGImageDestinationFinalize(dest))
        return data as Data
    }

    @Test func playsEveryFrameShrunk() throws {
        let image = try #require(AnimatedImage.decode(try gif(), maxPixels: 32, still: false))
        #expect(image.images?.count == 2)
        #expect(abs(image.duration - 0.4) < 0.01)
        #expect(max(image.size.width, image.size.height) <= 32)
    }

    @Test func reduceMotionKeepsTheFirstFrame() throws {
        let image = try #require(AnimatedImage.decode(try gif(), maxPixels: 32, still: true))
        #expect(image.images == nil)
    }
}

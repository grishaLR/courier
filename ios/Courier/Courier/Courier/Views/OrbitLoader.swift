import SwiftUI

/// The loading state, after the app icon: notification icons on the corners
/// of an icosahedron that turns on all three axes around the active
/// account's avatar (or around nothing, if there's no avatar yet). Icons on
/// the far side shrink, fade and pass behind the avatar. With Reduce Motion
/// on, it holds still. Fills the space it's given.
struct OrbitLoader: View {
    var avatarURL: URL?
    var label: String = "Loading"
    /// For previews and snapshots: an avatar already in hand, and a fixed
    /// moment of the animation instead of the clock.
    var avatarImage: Image? = nil
    var frozenAt: Double? = nil

    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    private let radius: CGFloat = 78
    private let iconSize: CGFloat = 30
    /// Camera distance in units of radius; smaller means more perspective.
    private let camera: Double = 3.2

    var body: some View {
        TimelineView(.animation(paused: reduceMotion)) { context in
            let t = frozenAt ?? (reduceMotion ? 0.8 : context.date.timeIntervalSinceReferenceDate)
            let points = Self.vertices.map { rotate($0, t: t) }

            ZStack {
                // Edges, faint, behind everything.
                Canvas { ctx, size in
                    let c = CGPoint(x: size.width / 2, y: size.height / 2)
                    for (a, b) in Self.edges {
                        let pa = project(points[a], center: c)
                        let pb = project(points[b], center: c)
                        let depth = (points[a].z + points[b].z) / 2 // -1 far … 1 near
                        var path = Path()
                        path.move(to: pa.point)
                        path.addLine(to: pb.point)
                        ctx.stroke(path,
                                   with: .color(Self.edgeColor.opacity(0.25 + 0.35 * (depth + 1) / 2)),
                                   style: StrokeStyle(lineWidth: 2.5, lineCap: .round))
                    }
                }
                .zIndex(-10)

                if avatarImage != nil || avatarURL != nil {
                    Group {
                        if let avatarImage {
                            avatarImage.resizable().scaledToFill()
                        } else {
                            AsyncImage(url: avatarURL) { phase in
                                if let image = phase.image {
                                    image.resizable().scaledToFill()
                                } else {
                                    Color.clear
                                }
                            }
                        }
                    }
                    .frame(width: 64, height: 64)
                    .clipShape(Circle())
                    .overlay(Circle().strokeBorder(Self.edgeColor, lineWidth: 2))
                    .zIndex(0)
                }

                ForEach(Self.vertices.indices, id: \.self) { i in
                    let p = points[i]
                    let proj = project(p, center: .zero)
                    let near = (p.z + 1) / 2 // 0 far … 1 near
                    let icon = Self.icons[i % Self.icons.count]
                    // The backing stays opaque so edges never show through;
                    // only the colour fades with distance.
                    let shade = icon.color.opacity(0.5 + 0.5 * near)
                    Image(systemName: icon.symbol)
                        .font(.system(size: 13, weight: .bold))
                        .foregroundStyle(shade)
                        .frame(width: iconSize, height: iconSize)
                        .background(Circle().fill(Color("BackgroundColor")))
                        .overlay(Circle().strokeBorder(shade, lineWidth: 2))
                        .scaleEffect(proj.scale)
                        .offset(x: proj.point.x, y: proj.point.y)
                        // In front of the avatar only on the near side.
                        .zIndex(p.z)
                }
            }
            .frame(width: radius * 2 + 60, height: radius * 2 + 60)
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(label)
    }

    // MARK: - Geometry

    struct Vec { var x, y, z: Double }

    /// Turns at different, unrelated rates about all three axes, so the
    /// shape never settles into one plane of motion.
    private func rotate(_ v: Vec, t: Double) -> Vec {
        let (ax, ay, az) = (t * 0.37, t * 0.53, t * 0.19)
        // About X
        var p = Vec(x: v.x, y: v.y * cos(ax) - v.z * sin(ax), z: v.y * sin(ax) + v.z * cos(ax))
        // About Y
        p = Vec(x: p.x * cos(ay) + p.z * sin(ay), y: p.y, z: -p.x * sin(ay) + p.z * cos(ay))
        // About Z
        p = Vec(x: p.x * cos(az) - p.y * sin(az), y: p.x * sin(az) + p.y * cos(az), z: p.z)
        return p
    }

    private func project(_ p: Vec, center: CGPoint) -> (point: CGPoint, scale: CGFloat) {
        let s = camera / (camera - p.z)
        return (CGPoint(x: center.x + p.x * radius * s, y: center.y + p.y * radius * s), s)
    }

    /// The 12 corners of an icosahedron, on the unit sphere.
    private static let vertices: [Vec] = {
        let phi = (1 + sqrt(5.0)) / 2
        let raw: [Vec] = [
            Vec(x: 0, y: 1, z: phi), Vec(x: 0, y: -1, z: phi), Vec(x: 0, y: 1, z: -phi), Vec(x: 0, y: -1, z: -phi),
            Vec(x: 1, y: phi, z: 0), Vec(x: -1, y: phi, z: 0), Vec(x: 1, y: -phi, z: 0), Vec(x: -1, y: -phi, z: 0),
            Vec(x: phi, y: 0, z: 1), Vec(x: -phi, y: 0, z: 1), Vec(x: phi, y: 0, z: -1), Vec(x: -phi, y: 0, z: -1),
        ]
        return raw.map { v in
            let n = sqrt(v.x * v.x + v.y * v.y + v.z * v.z)
            return Vec(x: v.x / n, y: v.y / n, z: v.z / n)
        }
    }()

    /// The 30 edges: pairs of corners at the shortest distance apart.
    private static let edges: [(Int, Int)] = {
        var out: [(Int, Int)] = []
        for i in vertices.indices {
            for j in vertices.indices where j > i {
                let a = vertices[i], b = vertices[j]
                let dot = a.x * b.x + a.y * b.y + a.z * b.z
                if dot > 0.4 { out.append((i, j)) } // neighbours: ≈0.447
            }
        }
        return out
    }()

    // Colours from the app icon.
    private static let edgeColor = Color(red: 0.24, green: 0.10, blue: 0.50)
    private static let icons: [(symbol: String, color: Color)] = [
        ("heart.fill", Color(red: 0.92, green: 0.34, blue: 0.34)),
        ("hand.thumbsup.fill", Color(red: 0.40, green: 0.83, blue: 0.78)),
        ("star.fill", Color(red: 0.93, green: 0.78, blue: 0.25)),
        ("arrowshape.turn.up.left.fill", Color(red: 0.35, green: 0.66, blue: 0.90)),
        ("face.smiling", Color(red: 0.88, green: 0.64, blue: 0.35)),
        ("calendar", Color(red: 0.42, green: 0.55, blue: 1.00)),
    ]
}

#Preview("With avatar") {
    OrbitLoader(avatarURL: URL(string: "https://cdn.bsky.app/img/avatar/plain/did:plc:z72i7hdynmk6r22z27h6tvur/bafkreihwihm6kpd6zuwhhlro75p5qks5qtrcu55jp3gddbfjsieiv7wuka@jpeg"))
        .background(Color("BackgroundColor"))
}

#Preview("No avatar") {
    OrbitLoader()
        .background(Color("BackgroundColor"))
}
